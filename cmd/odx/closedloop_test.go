package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func bodyOf(t *testing.T, r recorded) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(r.body), &m); err != nil {
		t.Fatalf("body %q: %v", r.body, err)
	}
	return m
}

func TestMeasureAutoSendsTheRequest(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/measure/auto": `{"measurements":[{"id":"m1","name":"seat L","channel":-1,"origin":"recording"}]}`})
	code, out, errs := runCLI(t, gw.URL, "measure", "auto", "L", "--level", "-30", "--cal", "7012345-90", "--purpose", "validation", "--subject", "seat", "--seconds", "3")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	b := bodyOf(t, (*got)[0])
	sw, _ := b["sweep"].(map[string]any)
	if b["side"] != "L" || b["levelDb"] != -30.0 || b["cal"] != "7012345-90" || b["purpose"] != "validation" || b["subject"] != "seat" || sw["seconds"] != 3.0 {
		t.Fatalf("body %v", b)
	}
	if !strings.Contains(out, "m1") {
		t.Fatalf("output %q", out)
	}
	if code, _, _ := runCLI(t, gw.URL, "measure", "auto", "C"); code != 2 {
		t.Fatal("side C accepted")
	}
}

func TestValidateNowPrintsTheReport(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/validate/now": `{"measurements":[{"id":"a"},{"id":"b"}],"tag":"validate-1","page":"/validate.html?left=a&right=b"}`})
	code, out, errs := runCLI(t, gw.URL, "validate", "now", "--level", "-28")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	if b := bodyOf(t, (*got)[0]); b["levelDb"] != -28.0 {
		t.Fatalf("body %v", b)
	}
	if !strings.Contains(out, "odx validate --left a --right b") || !strings.Contains(out, "validate-1") {
		t.Fatalf("output %q", out)
	}
}

func TestPlayCommands(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/play": `{"title":"odx pink noise L","seconds":30}`})
	if code, _, errs := runCLI(t, gw.URL, "play", "noise", "L", "--level", "-30", "--seconds", "10"); code != 0 {
		t.Fatalf("play noise: %s", errs)
	}
	b := bodyOf(t, (*got)[0])
	if b["kind"] != "noise" || b["side"] != "L" || b["levelDb"] != -30.0 || b["noise"].(map[string]any)["seconds"] != 10.0 {
		t.Fatalf("body %v", b)
	}
	if code, _, _ := runCLI(t, gw.URL, "play", "noise"); code != 2 {
		t.Fatal("noise without a level accepted")
	}
	if code, _, errs := runCLI(t, gw.URL, "play", "music", "Album/song.flac", "both", "--volume", "-35"); code != 0 {
		t.Fatalf("play music: %s", errs)
	}
	if b := bodyOf(t, (*got)[1]); b["path"] != "Album/song.flac" || b["side"] != "both" || b["volumeDb"] != -35.0 {
		t.Fatalf("music body %v", b)
	}
	if code, _, _ := runCLI(t, gw.URL, "play", "stop"); code != 0 || (*got)[2].path != "/api/play/stop" {
		t.Fatal("play stop")
	}
}

func TestLiveAndCaptureCommands(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"POST /api/live":           `{"id":"x","title":"song","running":true}`,
		"GET /api/live":            `{"session":{"id":"x","title":"song","side":"both","running":true,"status":{"locked":true,"driftPpm":12.5,"position":30},"states":[{"label":"flat · EQ off","seconds":20,"current":true}]}}`,
		"GET /api/capture/devices": `{"devices":[{"index":1,"name":"Umik-1"}],"device":{"name":"Umik-1"}}`,
	})
	if code, _, errs := runCLI(t, gw.URL, "live", "start", "Album/song.flac", "R", "--cal", "c1"); code != 0 {
		t.Fatalf("live start: %s", errs)
	}
	if b := bodyOf(t, (*got)[0]); b["path"] != "Album/song.flac" || b["side"] != "R" || b["cal"] != "c1" {
		t.Fatalf("body %v", b)
	}
	_, out, _ := runCLI(t, gw.URL, "live")
	if !strings.Contains(out, "+12.5 ppm") || !strings.Contains(out, "flat · EQ off") {
		t.Fatalf("live status %q", out)
	}
	_, out, _ = runCLI(t, gw.URL, "capture")
	if !strings.Contains(out, "* [1] Umik-1") {
		t.Fatalf("devices %q", out)
	}
}
