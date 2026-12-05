package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

// auditionState is GET /api/audition, as far as the CLI reads it.
type auditionState struct {
	State   string   `json:"state"`
	Playing string   `json:"playing"`
	Profile string   `json:"profile"`
	GainDB  *float64 `json:"gainDb"`
	Peaks   *struct {
		InstalledDB float64 `json:"installedDb"`
		CandidateDB float64 `json:"candidateDb"`
	} `json:"peaks"`
	EQ      string `json:"eq"`
	EQBands int    `json:"eqBands"`
	LeaseMs int64  `json:"leaseMs"`
	Last    *struct {
		Reason   string `json:"reason"`
		Restored bool   `json:"restored"`
		Error    string `json:"error"`
	} `json:"last"`
	Pending string `json:"pending"`
	Ready   struct {
		OK  bool   `json:"ok"`
		Why string `json:"why"`
	} `json:"ready"`
}

// audition is `odx audition`: hear a design on the music the gateway streams, A/B against the installed profile.
func (c *cli) audition(args []string) error {
	verb := "status"
	if len(args) > 0 {
		verb, args = args[0], args[1:]
	}
	switch verb {
	case "status":
		return c.auditionDo("GET", "/api/audition", nil)
	case "start":
		return c.auditionStart(args)
	case "a", "A", "installed":
		return c.auditionDo("POST", "/api/audition/select", map[string]string{"play": "installed"})
	case "b", "B", "candidate":
		return c.auditionDo("POST", "/api/audition/select", map[string]string{"play": "candidate"})
	case "keepalive":
		return c.auditionDo("POST", "/api/audition/keepalive", nil)
	case "stop":
		return c.auditionDo("POST", "/api/audition/stop", nil)
	}
	return fmt.Errorf("%w: audition wants status, start, a, b, keepalive or stop", errUsage)
}

func (c *cli) auditionDo(method, path string, body any) error {
	var st auditionState
	if c.json {
		return c.requestRaw(method, path, body)
	}
	if err := c.request(method, path, body, &st); err != nil {
		return err
	}
	c.printAudition(&st)
	return nil
}

// requestRaw prints the gateway's own answer (--json).
func (c *cli) requestRaw(method, path string, body any) error {
	var raw json.RawMessage
	if err := c.request(method, path, body, &raw); err != nil {
		return err
	}
	_, err := c.out.Write(append(raw, '\n'))
	return err
}

func (c *cli) printAudition(st *auditionState) {
	switch st.State {
	case "running":
		which := "A (installed)"
		if st.Playing == "candidate" {
			which = "B (new filter)"
		}
		fmt.Fprintf(c.out, "auditioning against %q: playing %s\n", st.Profile, which)
		if st.GainDB != nil {
			fmt.Fprintf(c.out, "  both at %.1f dB", *st.GainDB)
			if st.Peaks != nil {
				fmt.Fprintf(c.out, " (peak gain: installed %+.1f dB, new %+.1f dB; nothing plays above 0 dB)", st.Peaks.InstalledDB, st.Peaks.CandidateDB)
			}
			fmt.Fprintln(c.out)
		}
		switch st.EQ {
		case "gateway":
			fmt.Fprintf(c.out, "  the profile's room EQ (%d bands) runs in the gateway, on both\n", st.EQBands)
		case "unit":
			fmt.Fprintf(c.out, "  the profile's room EQ (%d bands) stays on the unit, on both\n", st.EQBands)
		}
	case "ending":
		fmt.Fprintln(c.out, "the audition is ending")
	default:
		fmt.Fprintln(c.out, "no audition is running")
		if st.Last != nil {
			fmt.Fprintf(c.out, "  the last ended: %s", st.Last.Reason)
			if st.Last.Restored {
				fmt.Fprint(c.out, "; unit put back")
			}
			fmt.Fprintln(c.out)
			if st.Last.Error != "" {
				fmt.Fprintf(c.out, "  %s\n", st.Last.Error)
			}
		}
		if st.Pending != "" {
			fmt.Fprintf(c.out, "  %q is still in its bypass: odx audition stop puts it back\n", st.Pending)
		}
		if !st.Ready.OK && st.Ready.Why != "" {
			fmt.Fprintf(c.out, "  cannot start now: %s\n", st.Ready.Why)
		}
	}
}

// auditionStart starts an audition of the design the flags describe. Unless detached it stays in the foreground:
// keys switch (a, b, Enter toggles), q or the end of input stops, and it keeps the audition alive meanwhile.
func (c *cli) auditionStart(args []string) error {
	fl := flag.NewFlagSet("audition start", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	design := designFlags(fl)
	detach := fl.Bool("detach", false, "start and return; the audition then ends after its lease unless kept alive")
	if err := fl.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	body, err := design()
	if err != nil {
		return err
	}
	if body["left"] == "" || body["right"] == "" {
		return fmt.Errorf("%w: the audition needs both --left and --right (the same ID twice puts one design on both)", errUsage)
	}
	var raw json.RawMessage
	if err := c.request("POST", "/api/audition", body, &raw); err != nil {
		return err
	}
	var st auditionState
	if err := json.Unmarshal(raw, &st); err != nil {
		return fmt.Errorf("the gateway's answer: %w", err)
	}
	if c.json {
		if _, err := c.out.Write(append(raw, '\n')); err != nil {
			return err
		}
	} else {
		c.printAudition(&st)
	}
	if *detach {
		if !c.json {
			fmt.Fprintln(c.out, "switch with odx audition a / odx audition b; odx audition stop ends it (or it ends after the lease without odx audition keepalive)")
		}
		return nil
	}
	return c.auditionLoop(&st)
}

// interrupts is how the foreground audition hears Ctrl-C; nil is signal.Notify (tests set it).
var interrupts func() (<-chan os.Signal, func())

func (c *cli) auditionLoop(st *auditionState) error {
	in := stdin
	if in == nil {
		in = os.Stdin
	}
	notify := interrupts
	if notify == nil {
		notify = func() (<-chan os.Signal, func()) {
			ch := make(chan os.Signal, 1)
			signal.Notify(ch, os.Interrupt, syscall.SIGTERM)
			return ch, func() { signal.Stop(ch) }
		}
	}
	sigs, release := notify()
	defer release()
	if !c.json {
		fmt.Fprintln(c.out, "a, b, Enter to switch, q to stop")
	}
	var mu sync.Mutex // the keepalive, the keys and the stop share c
	quit := make(chan struct{})
	defer close(quit)
	every := time.Duration(st.LeaseMs) * time.Millisecond / 3
	if every <= 0 {
		every = 30 * time.Second
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				mu.Lock()
				_ = c.request("POST", "/api/audition/keepalive", nil, nil)
				mu.Unlock()
			}
		}
	}()
	lines := make(chan string)
	go func() { // the keys, read apart so Ctrl-C is heard while waiting for one
		defer close(lines)
		sc := bufio.NewScanner(in)
		for sc.Scan() {
			select {
			case lines <- sc.Text():
			case <-quit:
				return
			}
		}
	}()
	playing := st.Playing
	for {
		var line string
		var ok bool
		select {
		case <-sigs:
			return c.auditionStop(&mu)
		case line, ok = <-lines:
		}
		if !ok {
			return c.auditionStop(&mu) // the end of input ends the audition too: nothing would keep it alive
		}
		want := ""
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "a":
			want = "installed"
		case "b":
			want = "candidate"
		case "":
			want = "candidate"
			if playing == "candidate" {
				want = "installed"
			}
		case "q", "quit", "stop":
			return c.auditionStop(&mu)
		default:
			fmt.Fprintln(c.out, "a, b, Enter to switch, q to stop")
			continue
		}
		var next auditionState
		mu.Lock()
		err := c.request("POST", "/api/audition/select", map[string]string{"play": want}, &next)
		mu.Unlock()
		if err != nil { // the audition may still hold the unit in its bypass: end it, then say why
			return errors.Join(err, c.auditionStop(&mu))
		}
		playing = next.Playing
		switch {
		case c.json:
			fmt.Fprintf(c.out, "{\"playing\":%q}\n", playing)
		case playing == "candidate":
			fmt.Fprintln(c.out, "B (new filter)")
		default:
			fmt.Fprintln(c.out, "A (installed)")
		}
	}
}

func (c *cli) auditionStop(mu *sync.Mutex) error {
	var st auditionState
	mu.Lock()
	err := c.request("POST", "/api/audition/stop", nil, &st)
	mu.Unlock()
	if err != nil {
		return err
	}
	if !c.json {
		c.printAudition(&st)
	}
	return nil
}
