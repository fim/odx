package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
)

// defaultGroupsPath sits beside the measurements directory, never inside it (its loader takes every .json file there
// for a measurement).
func defaultGroupsPath() string {
	return filepath.Join(filepath.Dir(defaultDataDir()), "measurement-groups.json")
}

// insideDir reports whether path is dir or lies under it, comparing absolute, cleaned paths so that a relative and
// an absolute spelling of the same place agree. A path that cannot be made absolute counts as inside: refusing is
// the safe answer.
func insideDir(dir, path string) bool {
	d, err1 := filepath.Abs(dir)
	p, err2 := filepath.Abs(path)
	if err1 != nil || err2 != nil {
		return true
	}
	rel, err := filepath.Rel(d, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// averageFlags are the averaging settings shared by `measure group show` and `roomeq --group`.
type averageFlags struct {
	method, normalize *string
	centre            *float64
}

func (a *averageFlags) register(fl *flag.FlagSet) {
	a.method = fl.String("method", "", "how positions combine: power (RMS, default) or db")
	a.normalize = fl.String("normalize", "", "band (match the positions at 300-600 Hz, default) or none")
	a.centre = fl.Float64("centre-weight", math.NaN(), "weight of each side's first (centre) position against 1 for the others")
}

func (a *averageFlags) set() bool {
	return *a.method != "" || *a.normalize != "" || !math.IsNaN(*a.centre)
}

// options checks the flags and returns them in the gateway's "average" shape; empty when none were given.
func (a *averageFlags) options() (map[string]any, error) {
	o := map[string]any{}
	switch *a.method {
	case "":
	case "power", "db":
		o["method"] = *a.method
	default:
		return nil, fmt.Errorf("%w: --method is power or db", errUsage)
	}
	switch *a.normalize {
	case "":
	case "band", "none":
		o["normalize"] = *a.normalize
	default:
		return nil, fmt.Errorf("%w: --normalize is band or none", errUsage)
	}
	if !math.IsNaN(*a.centre) {
		if !(*a.centre > 0 && *a.centre <= 10) {
			return nil, fmt.Errorf("%w: --centre-weight must be above 0 and at most 10", errUsage)
		}
		o["centreWeight"] = *a.centre
	}
	return o, nil
}

func groupPath(name string) string { return "/api/measure-groups/" + url.PathEscape(name) }

// splitIDs reads a comma-separated ID list.
func splitIDs(s string) []string {
	var out []string
	for _, id := range strings.Split(s, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

// measureGroup lists, defines, shows and deletes measurement groups.
func (c *cli) measureGroup(args []string) error {
	if len(args) == 0 || args[0] == "ls" {
		return c.groupList()
	}
	sub, rest := args[0], args[1:]
	if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
		switch sub {
		case "create", "show", "rm":
			return fmt.Errorf("%w: measure group %s NAME", errUsage, sub)
		case "rename":
			return fmt.Errorf("%w: measure group rename NAME NEW", errUsage)
		}
		return fmt.Errorf("%w: measure group [ls|create|show|rename|rm]", errUsage)
	}
	name, flags := rest[0], rest[1:]
	switch sub {
	case "create":
		fl := flag.NewFlagSet("measure group create", flag.ContinueOnError)
		fl.SetOutput(io.Discard)
		left := fl.String("left", "", "left-side measurement IDs, comma-separated, centre position first")
		right := fl.String("right", "", "right-side measurement IDs, comma-separated, centre position first")
		if err := fl.Parse(flags); err != nil {
			return fmt.Errorf("%w: %v", errUsage, err)
		}
		body := map[string][]string{"left": splitIDs(*left), "right": splitIDs(*right)}
		if len(body["left"]) == 0 && len(body["right"]) == 0 {
			return fmt.Errorf("%w: measure group create NAME --left ID,ID,… [--right ID,ID,…]", errUsage)
		}
		var g struct {
			Name        string
			Left, Right []string
		}
		if err := c.request("PUT", groupPath(name), body, &g); err != nil {
			return err
		}
		if c.json {
			return json.NewEncoder(c.out).Encode(g)
		}
		fmt.Fprintf(c.out, "group %s: %d left, %d right positions\n", g.Name, len(g.Left), len(g.Right))
		return nil
	case "show":
		return c.groupShow(name, flags)
	case "rm":
		if len(flags) != 0 {
			return fmt.Errorf("%w: measure group rm NAME", errUsage)
		}
		if err := c.request("DELETE", groupPath(name), nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "deleted group %s\n", name)
		return nil
	case "rename":
		if len(flags) != 1 {
			return fmt.Errorf("%w: measure group rename NAME NEW", errUsage)
		}
		var g struct{ Name string }
		if err := c.request("POST", groupPath(name)+"/rename", map[string]string{"to": flags[0]}, &g); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "renamed group %s to %s\n", name, g.Name)
		return nil
	}
	return fmt.Errorf("%w: measure group [ls|create|show|rm]", errUsage)
}

func (c *cli) groupList() error {
	var res struct {
		Groups []struct {
			Name                 string
			Left, Right, Missing []string
		}
	}
	if err := c.request("GET", "/api/measure-groups", nil, &res); err != nil {
		return err
	}
	if c.json {
		return json.NewEncoder(c.out).Encode(res)
	}
	if len(res.Groups) == 0 {
		fmt.Fprintln(c.out, "no measurement groups")
		return nil
	}
	tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "GROUP\tLEFT\tRIGHT\t")
	for _, g := range res.Groups {
		note := ""
		if len(g.Missing) > 0 {
			note = "missing: " + strings.Join(g.Missing, ", ")
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", g.Name, strings.Join(g.Left, ","), strings.Join(g.Right, ","), note)
	}
	return tw.Flush()
}

// groupShow prints each side's averaged response and the spread across positions, thinned to 1/3 octave.
func (c *cli) groupShow(name string, flags []string) error {
	fl := flag.NewFlagSet("measure group show", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	var avg averageFlags
	avg.register(fl)
	smooth := fl.String("smooth", "", "smoothing of each position in octaves, e.g. 1/6 (default) or 1/3")
	if err := fl.Parse(flags); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	o, err := avg.options()
	if err != nil {
		return err
	}
	q := url.Values{}
	for k, v := range o {
		q.Set(k, fmt.Sprint(v))
	}
	if *smooth != "" {
		oct, err := parseOctaves(*smooth)
		if err != nil || !(oct >= 1.0/48 && oct <= 1) {
			return fmt.Errorf("%w: --smooth is 1/48 to 1 octave", errUsage)
		}
		q.Set("smooth", strconv.FormatFloat(oct, 'f', -1, 64))
	}
	path := groupPath(name) + "/average"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	if c.json {
		var raw json.RawMessage
		if err := c.request("GET", path, nil, &raw); err != nil {
			return err
		}
		_, err := c.out.Write(append(raw, '\n'))
		return err
	}
	var res struct {
		Name, Method, Normalize string
		Sides                   []struct {
			Channel string
			Members []struct {
				ID, Name string
				OffsetDB float64 `json:"offsetDb"`
			}
			Hz, DB, Min, Max, Std []float64
		}
	}
	if err := c.request("GET", path, nil, &res); err != nil {
		return err
	}
	fmt.Fprintf(c.out, "group %s: %s average, normalisation %s\n", res.Name, res.Method, res.Normalize)
	for _, s := range res.Sides {
		fmt.Fprintf(c.out, "%s, %d positions:\n", s.Channel, len(s.Members))
		for i, m := range s.Members {
			fmt.Fprintf(c.out, "  %d. %s (%s), level %+.1f dB\n", i+1, m.Name, m.ID, m.OffsetDB)
		}
		if n := len(s.Hz); len(s.DB) != n || len(s.Min) != n || len(s.Max) != n || len(s.Std) != n {
			return fmt.Errorf("the gateway's average for %s has curves of different lengths", s.Channel)
		}
		tw := tabwriter.NewWriter(c.out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  FREQ\tAVERAGE\tMIN\tMAX\tSPREAD (σ)")
		next := 0.0
		for i, hz := range s.Hz {
			if hz < next*math.Pow(2, -1.0/96) {
				continue
			}
			fmt.Fprintf(tw, "  %.1f Hz\t%+.1f\t%+.1f\t%+.1f\t%.1f\n", hz, s.DB[i], s.Min[i], s.Max[i], s.Std[i])
			next = hz * math.Pow(2, 1.0/3)
		}
		tw.Flush()
	}
	return nil
}
