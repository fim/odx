package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pointJSON = `{"id":"ab12cd34","at":"2026-11-14T10:15:00Z","reason":"validate","run":"validate-20261114-101500","profile":"listening room","bypassed":true,"eqOff":false,"bands":[{"Fc":50,"dB":-3,"Q":4}],"eqSet":"mine","matches":false,"live":false}`

func TestRestorePointCLI(t *testing.T) {
	// show (the default): what a run found on the unit, and whether it is back.
	gw, got := fakeGateway(t, map[string]string{"GET /api/restore-point": pointJSON})
	for _, args := range [][]string{{"restore-point"}, {"restore-point", "show"}} {
		code, out, errs := runCLI(t, gw.URL, args...)
		if code != 0 || !strings.Contains(out, "listening room (bypassed)") || !strings.Contains(out, `EQ set "mine"`) || !strings.Contains(out, "validate-20261114-101500") || !strings.Contains(out, "not back") {
			t.Fatalf("%v: exit %d %q %q", args, code, out, errs)
		}
	}
	if (*got)[0].method != "GET" || (*got)[0].path != "/api/restore-point" {
		t.Fatalf("sent %+v", *got)
	}
	// A disturbed point: somebody else changed the unit under the run, so nothing goes back unless a person asks.
	dist, _ := fakeGateway(t, map[string]string{"GET /api/restore-point": strings.Replace(pointJSON, `"live":false`, `"live":false,"disturbed":true`, 1)})
	if code, out, errs := runCLI(t, dist.URL, "restore-point", "show"); code != 0 || !strings.Contains(out, "someone else changed the unit") || strings.Contains(out, "not heard from") {
		t.Fatalf("disturbed: exit %d %q %q", code, out, errs)
	}
	none, _ := fakeGateway(t, map[string]string{"GET /api/restore-point": `null`})
	if code, out, _ := runCLI(t, none.URL, "restore-point"); code != 0 || !strings.Contains(out, "no restore point") {
		t.Fatalf("none: exit %d %q", code, out)
	}

	// restore: one request, every step said.
	gw, got = fakeGateway(t, map[string]string{"POST /api/restore-point/restore": `{"restored":true,"pending":false,"steps":[{"what":"1 EQ band on \"listening room\"","ok":true},{"what":"profile \"tweeter\"","ok":true}]}`})
	code, out, errs := runCLI(t, gw.URL, "restore-point", "restore")
	if code != 0 || !strings.Contains(out, "put back") || !strings.Contains(out, `1 EQ band on "listening room"`) {
		t.Fatalf("restore: exit %d %q %q", code, out, errs)
	}
	if (*got)[0].path != "/api/restore-point/restore" || (*got)[0].body != `{}` {
		t.Fatalf("sent %+v", *got)
	}
	// A step that failed is an error, with the step and the reason.
	bad, _ := fakeGateway(t, map[string]string{"POST /api/restore-point/restore": `{"restored":false,"pending":true,"steps":[{"what":"1 EQ band on \"listening room\"","ok":false,"error":"write refused"},{"what":"profile \"tweeter\"","ok":true}]}`})
	if code, out, errs := runCLI(t, bad.URL, "restore-point", "restore"); code == 0 || !strings.Contains(out+errs, "write refused") || !strings.Contains(out+errs, "still pending") {
		t.Fatalf("partial: exit %d %q %q", code, out, errs)
	}
	nothing, _ := fakeGateway(t, map[string]string{"POST /api/restore-point/restore": `{"restored":false,"pending":false,"steps":[]}`})
	if code, out, _ := runCLI(t, nothing.URL, "restore-point", "restore"); code != 0 || !strings.Contains(out, "no restore point") {
		t.Fatalf("nothing pending: exit %d %q", code, out)
	}

	// release: nothing is written to the unit.
	gw, got = fakeGateway(t, map[string]string{"POST /api/restore-point/release": `{"released":true}`})
	if code, out, errs := runCLI(t, gw.URL, "restore-point", "release"); code != 0 || !strings.Contains(out, "released") {
		t.Fatalf("release: exit %d %q %q", code, out, errs)
	}
	if (*got)[0].path != "/api/restore-point/release" || (*got)[0].body != `{}` {
		t.Fatalf("sent %+v", *got)
	}
	for _, args := range [][]string{{"restore-point", "now"}, {"restore-point", "restore", "x"}} {
		if code, _, _ := runCLI(t, gw.URL, args...); code != 2 {
			t.Fatalf("%v was accepted", args)
		}
	}
}

func TestRestorePointFileDefaultsBesideTheOtherStores(t *testing.T) {
	if got, want := defaultRestorePointPath(), filepath.Join(filepath.Dir(defaultDataDir()), "restore-point.json"); got != want {
		t.Fatalf("defaultRestorePointPath = %q, want %q", got, want)
	}
	data := filepath.Join(t.TempDir(), "measurements")
	var errb bytes.Buffer
	args := []string{"--data-dir", data, "--restore-point", filepath.Join(data, "restore-point.json"), "--listen", "127.0.0.1:0", "--mcp", "off"}
	if code := serve(args, &errb); code != 2 || !strings.Contains(errb.String(), "must not be inside --data-dir") {
		t.Fatalf("exit %d, %q", code, errb.String())
	}
}

// serve --restore-idle (env ODX_RESTORE_IDLE) sets how long a silent run's restore point waits before the gateway
// puts it back by itself: 0 the default, negative never.
func TestServeRestoreIdle(t *testing.T) {
	for env, want := range map[string]time.Duration{"": 0, "90s": 90 * time.Second, "5m": 5 * time.Minute, "-1s": -time.Second, "0": 0} {
		if got, err := envDuration("ODX_RESTORE_IDLE", func(string) string { return env }); err != nil || got != want {
			t.Errorf("ODX_RESTORE_IDLE=%q: %v, %v; want %v", env, got, err, want)
		}
	}
	if _, err := envDuration("ODX_RESTORE_IDLE", func(string) string { return "soon" }); err == nil || !strings.Contains(err.Error(), "ODX_RESTORE_IDLE") {
		t.Errorf("a value that is no duration: %v", err)
	}
	var errb bytes.Buffer
	if code := serve([]string{"--help"}, &errb); code != 2 || !strings.Contains(errb.String(), "-restore-idle") || !strings.Contains(errb.String(), "ODX_RESTORE_IDLE") {
		t.Fatalf("serve --help: exit %d, restore-idle not in: %s", code, errb.String())
	}
	errb.Reset()
	if code := serve([]string{"--restore-idle", "soon", "--listen", "127.0.0.1:0", "--mcp", "off"}, &errb); code != 2 {
		t.Fatalf("--restore-idle soon: exit %d, %q", code, errb.String())
	}
	t.Setenv("ODX_RESTORE_IDLE", "soon")
	errb.Reset()
	if code := serve([]string{"--listen", "127.0.0.1:0", "--mcp", "off"}, &errb); code != 2 || !strings.Contains(errb.String(), "ODX_RESTORE_IDLE") {
		t.Fatalf("ODX_RESTORE_IDLE=soon: exit %d, %q", code, errb.String())
	}
}

// serve --live-dump (env ODX_LIVE_DUMP) names where live measurements leave what their engine was given.
func TestServeLiveDumpIsOffered(t *testing.T) {
	var errb bytes.Buffer
	if code := serve([]string{"--help"}, &errb); code != 2 || !strings.Contains(errb.String(), "-live-dump") || !strings.Contains(errb.String(), "ODX_LIVE_DUMP") {
		t.Fatalf("serve --help: exit %d, live-dump not in: %s", code, errb.String())
	}
}
