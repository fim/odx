package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

const streamerJSON = `{"enabled":true,"frontends":[{"id":"slimproto","name":"Roon and Lyrion (Squeezebox)","on":true,"status":{"state":"ready","detail":"Visible to Roon"}}],
"session":{"source":"squeezebox","controller":"Roon","state":"playing","format":{"rate":44100,"channels":2,"bits":16},
"meta":{"title":"So What","artist":"Miles Davis","album":"Kind of Blue","artUrl":"","durationMs":545000},"positionMs":83000,"controls":["pause"]},
"output":{"selected":"wired","wired":{"available":true,"devices":[{"name":"DEQX USB","id":"u"}],"device":"DEQX USB","error":"","rate":48000,"resampled":true,"delayMs":250},
"wireless":{"available":true,"url":"http://10.0.0.2:7341/api/streamer/live.flac","playing":false,"delayMs":4000,"error":"","delayMeasured":false},"bitPerfect":false},
"volume":{"mode":"fixed"},"deqxInput":{"current":"optical1","wanted":"usb","matches":false}}`

func TestStreamerStatusSaysWhatPlaysWhereAndWhatIsOff(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/streamer": streamerJSON})
	code, out, errb := runCLI(t, gw.URL, "streamer")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	for _, want := range []string{
		"playing: Miles Davis — So What (squeezebox, Roon) 44.1 kHz 16 bit, 1:23",
		`output: wired, "DEQX USB" at 48 kHz, resampled by the system`,
		"volume from controllers: ignored",
		"DEQX input: optical1; this output plays into usb",
		"front end slimproto: ready (Visible to Roon)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "bit-perfect") {
		t.Errorf("a resampled output is called bit-perfect:\n%s", out)
	}
}

func TestStreamerCommandsSendTheAPIRequests(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"GET /api/streamer": `{"output":{"selected":""},"volume":{"mode":"fixed"}}`,
		"POST /api/streamer/test": `{"test":{"signal":"Pink noise, -30 dBFS","seconds":3},"output":{"selected":""}}`})
	for _, tc := range []struct {
		args       []string
		path, body string
	}{
		{[]string{"streamer", "output", "wired", "DEQX", "USB"}, "/api/streamer/output", `{"device":"DEQX USB","output":"wired"}`},
		{[]string{"streamer", "output", "wireless"}, "/api/streamer/output", `{"output":"wireless"}`},
		{[]string{"streamer", "output", "none"}, "/api/streamer/output", `{"output":""}`},
		{[]string{"streamer", "test", "sine", "3"}, "/api/streamer/test", `{"seconds":3,"signal":"sine"}`},
		{[]string{"streamer", "test"}, "/api/streamer/test", `{"signal":"pink"}`},
		{[]string{"streamer", "stop"}, "/api/streamer/control", `{"action":"stop"}`},
		{[]string{"streamer", "volume", "down"}, "/api/streamer/volume-mode", `{"mode":"down"}`},
		{[]string{"streamer", "frontend", "airplay", "off"}, "/api/streamer/frontend", `{"id":"airplay","on":false}`},
	} {
		*got = nil
		code, out, errb := runCLI(t, gw.URL, tc.args...)
		if code != 0 {
			t.Errorf("%v: exit %d: %s", tc.args, code, errb)
			continue
		}
		first := (*got)[0]
		if first.method != "POST" || first.path != tc.path || first.body != tc.body || first.contentType != "application/json" {
			t.Errorf("%v sent %s %s %s", tc.args, first.method, first.path, first.body)
		}
		if tc.args[1] == "test" && !strings.Contains(out, "no output") {
			t.Errorf("a test into no output does not say so: %q", out)
		}
	}
	for _, bad := range [][]string{{"streamer", "output"}, {"streamer", "output", "wireless", "x"}, {"streamer", "volume"}, {"streamer", "frontend", "upnp", "maybe"}, {"streamer", "dance"}, {"streamer", "test", "pink", "long"}} {
		if code, _, _ := runCLI(t, gw.URL, bad...); code == 0 {
			t.Errorf("%v was accepted", bad)
		}
	}
}

func TestFrontendsFlag(t *testing.T) {
	for in, want := range map[string]string{"": "", "off": "", "slimproto": "slimproto", "upnp, airplay,upnp": "upnp,airplay", "slimproto,upnp,airplay,spotify": "slimproto,upnp,airplay,spotify"} {
		got, err := parseFrontends(in)
		if err != nil || strings.Join(got, ",") != want {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	if _, err := parseFrontends("roon"); err == nil {
		t.Error("an unknown front end was accepted")
	}
	var out, errb bytes.Buffer
	if code := run(append([]string{"serve", "--frontends", "roon"}, offline...), &out, &errb); code != 2 || !strings.Contains(errb.String(), "not a front end") {
		t.Errorf("serve --frontends roon: exit %d, stderr %q", code, errb.String())
	}
}

func TestRoonFlag(t *testing.T) {
	if c, err := parseRoon("off"); err != nil || c != nil {
		t.Errorf("off: %+v %v", c, err)
	}
	for in, want := range map[string]string{"": "127.0.0.1:0", "on": "127.0.0.1:0", "10.0.0.5": "10.0.0.5:0", "10.0.0.5:9330": "10.0.0.5:9330", "core.local:9100": "core.local:9100", "[::1]:9330": "::1:9330"} {
		c, err := parseRoon(in)
		if err != nil || c == nil || fmt.Sprintf("%s:%d", orDefault(c.Host, "127.0.0.1"), c.Port) != want {
			t.Errorf("%q: %+v %v", in, c, err)
		}
	}
	for _, bad := range []string{"host:", "host:x", "host:70000", ":9330", "a b"} {
		if _, err := parseRoon(bad); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
	var out, errb bytes.Buffer
	if code := run(append(append([]string{"serve"}, offline...), "--roon", "host:x"), &out, &errb); code != 2 || !strings.Contains(errb.String(), "--roon") {
		t.Errorf("serve --roon host:x: exit %d, stderr %q", code, errb.String())
	}
}

func TestStreamerStatusSaysWhatRoonNeeds(t *testing.T) {
	js := strings.Replace(streamerJSON, `"volume":{"mode":"fixed"}`, `"volume":{"mode":"fixed"},"roon":{"state":"waiting for approval","core":"Mac mini","detail":"Enable “odx” in Roon → Settings → Extensions"}`, 1)
	gw, _ := fakeGateway(t, map[string]string{"GET /api/streamer": js})
	code, out, errb := runCLI(t, gw.URL, "streamer")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errb)
	}
	if !strings.Contains(out, "roon: waiting for approval (Mac mini): Enable “odx” in Roon → Settings → Extensions") {
		t.Errorf("status lacks the Roon line:\n%s", out)
	}
}
