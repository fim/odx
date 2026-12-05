package main

import (
	"bytes"
	"regexp"
	"strings"
	"testing"
)

// What a first `odx serve` does with no flags is the careful choice: a low volume ceiling, no network player
// advertised, read-only. The unit and its streamer are looked for under DEQX's factory host names.
func TestServeDefaults(t *testing.T) {
	var errb bytes.Buffer
	if code := serve([]string{"--help"}, &errb); code != 2 {
		t.Fatalf("serve --help: exit %d", code)
	}
	help := errb.String()
	for flag, def := range map[string]string{
		"max-volume": `(default -30)`,
		"max-sweep":  `(default -20)`,
		"max-noise":  `(default -25)`,
		"frontends":  `(default "off")`,
		"writes":     `(default "none")`,
		"mcp":        `(default "read")`,
		"unit":       `(default "deqxy3.local")`,
		"streamer":   `(default "deqx-gen-4.local")`,
	} {
		// A flag's entry runs from "  -name" to the next flag's.
		m := regexp.MustCompile(`(?s)\n  -` + flag + ` .*?(\n  -|$)`).FindString(help)
		if !strings.Contains(m, def) {
			t.Errorf("--%s: want %s in its help, got:\n%s", flag, def, m)
		}
	}
	if defaultMaxVolumeDB != -30 || factoryUnitHost != "deqxy3.local" || factoryStreamerHost != "deqx-gen-4.local" {
		t.Fatalf("defaults: %v %q %q", defaultMaxVolumeDB, factoryUnitHost, factoryStreamerHost)
	}
}

// The sweep and noise ceilings are never above --max-volume. Left at their defaults they follow it down (so the
// default volume ceiling, lower than both, is theirs too); one given above the volume ceiling is refused, never
// lowered quietly.
func TestSweepAndNoiseCeilingsFollowTheVolumeCeiling(t *testing.T) {
	for _, c := range []struct {
		maxVol, sweep, noise   float64
		sweepGiven, noiseGiven bool
		wantSweep, wantNoise   float64
		wantErr                string
	}{
		{maxVol: -30, sweep: -20, noise: -25, wantSweep: -30, wantNoise: -30},                                     // all defaults
		{maxVol: -10, sweep: -20, noise: -25, wantSweep: -20, wantNoise: -25},                                     // a raised ceiling: their own defaults
		{maxVol: -22, sweep: -20, noise: -25, wantSweep: -22, wantNoise: -25},                                     // between the two
		{maxVol: -10, sweep: -15, noise: -12, sweepGiven: true, noiseGiven: true, wantSweep: -15, wantNoise: -12}, // given, below the ceiling
		{maxVol: -30, sweep: -20, noise: -25, sweepGiven: true, wantErr: "--max-sweep -20.0 must not exceed --max-volume -30.0"},
		{maxVol: -30, sweep: -20, noise: -25, noiseGiven: true, wantErr: "--max-noise -25.0 must not exceed --max-volume -30.0"},
	} {
		sweep, noise, err := serveCeilings(c.maxVol, c.sweep, c.noise, c.sweepGiven, c.noiseGiven)
		if c.wantErr != "" {
			if err == nil || err.Error() != c.wantErr {
				t.Errorf("%+v: error %v, want %q", c, err, c.wantErr)
			}
			continue
		}
		if err != nil || sweep != c.wantSweep || noise != c.wantNoise {
			t.Errorf("%+v: got %v %v %v", c, sweep, noise, err)
		}
	}
}

// A plain `odx serve` starts: its default sweep and noise ceilings, above the default volume ceiling, are not an
// error. (--compare-key bogus ends the run after the ceilings are checked, before anything is opened.)
func TestServeStartsWithTheDefaultCeilings(t *testing.T) {
	var errb bytes.Buffer
	if code := serve([]string{"--listen", "127.0.0.1:0", "--mcp", "off", "--compare-key", "bogus"}, &errb); code != 2 || strings.Contains(errb.String(), "max-") {
		t.Fatalf("exit %d, %q", code, errb.String())
	}
	errb.Reset()
	if code := serve([]string{"--listen", "127.0.0.1:0", "--mcp", "off", "--compare-key", "bogus", "--max-sweep", "-20"}, &errb); code != 2 || !strings.Contains(errb.String(), "--max-sweep -20.0 must not exceed --max-volume -30.0") {
		t.Fatalf("--max-sweep above the default ceiling: exit %d, %q", code, errb.String())
	}
}

// odx setup on names DEQX's setup app where the gateway says it is (the unit it is configured for), never a host
// name of its own.
func TestSetupCLINamesTheConfiguredUnitsSetupApp(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"POST /api/setup": `{"setup":true,"setupUrl":"https://192.0.2.7:5432/"}`})
	code, out, errs := runCLI(t, gw.URL, "setup", "on")
	if code != 0 || !strings.Contains(out, "https://192.0.2.7:5432/") || strings.Contains(out, "deqxy3") {
		t.Fatalf("setup on: exit %d, %q %q", code, out, errs)
	}
	// A gateway that names no setup app: nothing is made up.
	gw, _ = fakeGateway(t, nil)
	code, out, errs = runCLI(t, gw.URL, "setup", "on")
	if code != 0 || !strings.Contains(out, "entering setup mode") || strings.Contains(out, "http") {
		t.Fatalf("setup on without a URL: exit %d, %q %q", code, out, errs)
	}
}

// The hint a gateway adds while it cannot reach the unit names the host it looks for and the flag that changes it.
func TestUnitHintNamesTheHostAndTheFlag(t *testing.T) {
	if got := unitHint(factoryUnitHost); !strings.Contains(got, "deqxy3.local") || !strings.Contains(got, "--unit") || !strings.Contains(got, "factory") {
		t.Fatalf("hint for the default: %q", got)
	}
	if got := unitHint("192.0.2.7"); !strings.Contains(got, "192.0.2.7") || !strings.Contains(got, "--unit") || strings.Contains(got, "deqxy3") {
		t.Fatalf("hint for a given host: %q", got)
	}
}
