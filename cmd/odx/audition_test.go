package main

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

const auditionRunning = `{"state":"running","playing":"installed","profile":"listening room","outputs":{"left":2,"right":3},"gainDb":-2.5,
"peaks":{"installedDb":-0.4,"candidateDb":2.5},"eq":"gateway","eqBands":4,"leaseMs":120000,"ready":{"ok":false,"why":"an audition is running"}}`

func TestAuditionStartDetachedSendsTheDesign(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/audition": auditionRunning})
	code, out, errs := runCLI(t, gw.URL, "audition", "start", "--left", "m0", "--right", "m1", "--boost", "4", "--detach")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if len(*got) != 1 || (*got)[0].path != "/api/audition" {
		t.Fatalf("requests %+v", *got)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[0].body), &body)
	if body["left"] != "m0" || body["right"] != "m1" || body["params"].(map[string]any)["boostDb"] != 4.0 || body["outputs"].(map[string]any)["left"] != 2.0 {
		t.Fatalf("body %v", body)
	}
	for _, want := range []string{"listening room", "installed", "-2.5 dB", "room EQ (4 bands) runs in the gateway", "odx audition b"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// TestAuditionStartInteractive: keys switch A/B (Enter toggles), q stops; the end of input stops too.
func TestAuditionStartInteractive(t *testing.T) {
	cand := strings.Replace(auditionRunning, `"playing":"installed"`, `"playing":"candidate"`, 1)
	gw, got := fakeGateway(t, map[string]string{
		"POST /api/audition":        auditionRunning,
		"POST /api/audition/select": cand,
		"POST /api/audition/stop":   `{"state":"off","last":{"reason":"stopped by the listener","restored":true},"ready":{"ok":true}}`,
	})
	stdin = strings.NewReader("b\n\nwhat\nq\n")
	defer func() { stdin = nil }()
	code, out, errs := runCLI(t, gw.URL, "audition", "start", "--left", "m0", "--right", "m1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var sel []string
	stopped := false
	for _, r := range *got {
		switch r.path {
		case "/api/audition/select":
			sel = append(sel, r.body)
		case "/api/audition/stop":
			stopped = true
		}
	}
	if len(sel) != 2 || sel[0] != `{"play":"candidate"}` || sel[1] != `{"play":"installed"}` {
		t.Fatalf("selects %v: b, then Enter toggles back to A", sel)
	}
	if !stopped {
		t.Fatal("q did not stop the audition")
	}
	if !strings.Contains(out, "a, b, Enter") || !strings.Contains(out, "unit put back") {
		t.Fatalf("output:\n%s", out)
	}

	got2 := got
	*got2 = nil
	stdin = strings.NewReader("")
	if code, _, errs := runCLI(t, gw.URL, "audition", "start", "--left", "m0", "--right", "m1"); code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if last := (*got)[len(*got)-1]; last.path != "/api/audition/stop" {
		t.Fatalf("the end of input left the audition running: %+v", *got)
	}
}

func TestAuditionVerbs(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"POST /api/audition/select":    auditionRunning,
		"POST /api/audition/keepalive": auditionRunning,
		"POST /api/audition/stop":      `{"state":"off","ready":{"ok":true}}`,
		"GET /api/audition":            `{"state":"off","last":{"reason":"the music stopped","restored":true},"ready":{"ok":false,"why":"nothing is playing to the gateway"}}`,
	})
	for _, c := range []struct {
		args       []string
		path, body string
	}{
		{[]string{"audition", "b"}, "/api/audition/select", `{"play":"candidate"}`},
		{[]string{"audition", "candidate"}, "/api/audition/select", `{"play":"candidate"}`},
		{[]string{"audition", "a"}, "/api/audition/select", `{"play":"installed"}`},
		{[]string{"audition", "keepalive"}, "/api/audition/keepalive", `{}`},
		{[]string{"audition", "stop"}, "/api/audition/stop", `{}`},
	} {
		*got = nil
		if code, _, errs := runCLI(t, gw.URL, c.args...); code != 0 {
			t.Fatalf("%v: exit %d: %s", c.args, code, errs)
		}
		if r := (*got)[0]; r.path != c.path || r.body != c.body {
			t.Fatalf("%v sent %s %s", c.args, r.path, r.body)
		}
	}
	code, out, _ := runCLI(t, gw.URL, "audition")
	if code != 0 || !strings.Contains(out, "no audition") || !strings.Contains(out, "the music stopped") || !strings.Contains(out, "nothing is playing") {
		t.Fatalf("status: %d\n%s", code, out)
	}
	if code, _, _ := runCLI(t, gw.URL, "audition", "louder"); code != 2 {
		t.Fatalf("an unknown verb: exit %d", code)
	}
	if code, _, _ := runCLI(t, gw.URL, "audition", "start", "--left", "m0"); code != 2 {
		t.Fatalf("start with one side: exit %d", code)
	}
}

// stopped is whether the CLI sent the audition's stop.
func stopped(got []recorded) bool {
	for _, r := range got {
		if r.path == "/api/audition/stop" {
			return true
		}
	}
	return false
}

// TestAuditionStopsWhenItCannotGoOn: a failed switch, or Ctrl-C, ends the audition rather than leaving the unit in
// its bypass until the lease runs out.
func TestAuditionStopsWhenItCannotGoOn(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"POST /api/audition":        auditionRunning,
		"POST /api/audition/select": `!{"error":"conflict: no audition is running"}`,
		"POST /api/audition/stop":   `{"state":"off","ready":{"ok":true}}`,
	})
	stdin = strings.NewReader("b\n")
	defer func() { stdin = nil }()
	if code, _, _ := runCLI(t, gw.URL, "audition", "start", "--left", "m0", "--right", "m1"); code == 0 {
		t.Fatal("a failed switch exited 0")
	}
	if !stopped(*got) {
		t.Fatalf("a failed switch left the audition running: %+v", *got)
	}

	*got = nil
	pr, pw := io.Pipe() // input that never ends, as a terminal's
	defer pw.Close()
	stdin = pr
	sig := make(chan os.Signal, 1)
	interrupts = func() (<-chan os.Signal, func()) { return sig, func() {} }
	defer func() { interrupts = nil }()
	done := make(chan int)
	go func() {
		code, _, _ := runCLI(t, gw.URL, "audition", "start", "--left", "m0", "--right", "m1")
		done <- code
	}()
	time.Sleep(100 * time.Millisecond)
	sig <- os.Interrupt
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Ctrl-C did not end the CLI")
	}
	if !stopped(*got) {
		t.Fatalf("Ctrl-C left the audition running: %+v", *got)
	}
}

func TestAuditionStartHonoursJSON(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"POST /api/audition": auditionRunning})
	code, out, errs := runCLI(t, gw.URL, "--json", "audition", "start", "--left", "m0", "--right", "m1", "--detach")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil || v["state"] != "running" {
		t.Fatalf("--json start printed %q (%v)", out, err)
	}
}
