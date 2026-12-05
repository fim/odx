package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

const measurementsJSON = `{"measurements":[
{"id":"20261110-210500-chR","name":"after pos 1 R","channel":-2,"at":"2026-11-10T21:05:00Z","origin":"recording","context":{"purpose":"validation","tag":"cmp-1","profile":"maple_v3","eqSet":"room","chain":"profile","eq":"applied","volumeDb":-32}},
{"id":"20261110-210400-chL","name":"after pos 1 L","channel":-1,"at":"2026-11-10T21:04:00Z","origin":"recording","context":{"purpose":"validation","tag":"cmp-1","profile":"maple_v3","eqSet":"room","chain":"profile","eq":"applied","volumeDb":-32}}],
"sessions":[{"id":"s-20261110-210400-chL","from":"2026-11-10T21:04:00Z","to":"2026-11-10T21:05:00Z","profile":"maple_v3","eqSet":"room","tag":"cmp-1","known":true,"purposes":["validation"],"count":2,"ids":["20261110-210400-chL","20261110-210500-chR"],"left":["20261110-210400-chL"],"right":["20261110-210500-chR"],"validated":true,"validationLeft":["20261110-210400-chL"],"validationRight":["20261110-210500-chR"]},
{"id":"s-x","from":"2026-11-10T20:04:00Z","to":"2026-11-10T20:05:00Z","known":true,"purposes":["validation"],"count":1,"ids":["x"],"left":[],"right":["x"],"validated":true,"validationLeft":[],"validationRight":["x"]}],"gapMin":30}`

const reportJSON = `{"validation":{"group":"after","left":["a"],"right":["b"]},"profile":{"name":"maple_v3","applied":true},"eq":{"source":"context","bands":[{"Fc":40,"dB":-6,"Q":4,"channel":"L"}]},
"sides":[{"channel":"L","levelDb":-30.2,"simulated":false,"pass":false,"members":[{"id":"a","name":"after pos 1 L","chain":"profile","eq":"applied","purpose":"validation"}],
 "bands":[{"hz":40,"lowHz":35,"highHz":44,"toleranceDb":3,"measuredDb":7.4,"targetDb":4,"deviationDb":3.4,"pass":false,"predictedDb":5,"errorDb":2.4},
          {"hz":1000,"lowHz":890,"highHz":1122,"toleranceDb":2,"measuredDb":0.3,"targetDb":0,"deviationDb":0.3,"pass":true,"predictedDb":0.1,"errorDb":0.2}],
 "decay":{"before":{"fraction":1,"bands":[{"hz":63,"edtS":0.8,"t20S":0.6,"edtReliable":true,"t20Reliable":true}]},"after":{"fraction":1,"bands":[{"hz":63,"edtS":0.5,"t20S":0.5,"edtReliable":true,"t20Reliable":true}]}},
 "preRing":{"id":"spk","source":"predicted","preEnergyDb":-38.5,"limitDb":-25,"pass":true,"prePeakDb":-41,"prePeakMs":3.2}}],
"lr":[{"hz":1000,"diffDb":0.4,"toleranceDb":2,"pass":true}],"lrLevelDb":0.3,
"summary":["Not yet: some checks are outside their limits (below).","Left: 1 of 2 bands within tolerance; worst +3.4 dB at 40 Hz (limit ±3 dB)."],"pass":false,"notes":["Left: whether the unit's EQ is in x is unverified."]}`

func TestMeasureLsFiltersByContext(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"GET /api/measurements": measurementsJSON})
	code, out, errs := runCLI(t, gw.URL, "measure", "ls", "--profile", "maple_v3", "--purpose", "validation", "--tag", "cmp-1", "--eq-set", "room")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	last := (*got)[len(*got)-1]
	q, _ := url.ParseQuery(last.query)
	if last.path != "/api/measurements" || q.Get("profile") != "maple_v3" || q.Get("purpose") != "validation" || q.Get("tag") != "cmp-1" || q.Get("eqSet") != "room" {
		t.Fatalf("request %+v", last)
	}
	for _, want := range []string{"20261110-210400-chL", "validation", "cmp-1", "maple_v3", "room", "after pos 1 L"} {
		if !strings.Contains(out, want) {
			t.Errorf("listing lacks %q:\n%s", want, out)
		}
	}
	code, out, _ = runCLI(t, gw.URL, "measure", "ls", "--sessions", "--since", "2026-11-10T20:00:00Z", "--gap", "45")
	q, _ = url.ParseQuery((*got)[len(*got)-1].query)
	if code != 0 || q.Get("since") != "2026-11-10T20:00:00Z" || q.Get("gap") != "45" {
		t.Fatalf("sessions: %d %v", code, q)
	}
	if !strings.Contains(out, "s-20261110-210400-chL") || !strings.Contains(out, "2 measurements") || !strings.Contains(out, "odx validate --left 20261110-210400-chL --right 20261110-210500-chR") {
		t.Errorf("sessions output:\n%s", out)
	}
	if !strings.Contains(out, "odx validate --right x\n") {
		t.Errorf("a one-sided session's command names only that side:\n%s", out)
	}
	for _, args := range [][]string{
		{"measure", "ls", "--purpose", "maybe"},
		{"measure", "ls", "--since", "yesterday"},
		{"measure", "ls", "stray"},
	} {
		if code, _, _ := runCLI(t, gw.URL, args...); code != 2 {
			t.Errorf("%v: exit %d, want a usage error", args, code)
		}
	}
}

func TestValidateCLI(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"GET /api/validate": reportJSON})
	code, out, errs := runCLI(t, gw.URL, "validate", "--group", "after", "--design-group", "before")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	q, _ := url.ParseQuery((*got)[len(*got)-1].query)
	if q.Get("group") != "after" || q.Get("designGroup") != "before" || q.Has("left") {
		t.Fatalf("query %v", q)
	}
	for _, want := range []string{"Not yet", "maple_v3", "40 Hz", "+3.4", "FAIL", "pass", "−38.5", "0.80 → 0.50", "unverified", "L − R"} {
		if !strings.Contains(out, want) {
			t.Errorf("report lacks %q:\n%s", want, out)
		}
	}
	code, _, errs = runCLI(t, gw.URL, "validate", "--left", "a,b", "--right", "c", "--design-left", "x", "--design-right", "y",
		"--simulate-eq", "--tol", "30-200:3,200-10000:2", "--speaker-left", "s", "--eq", "room", "--profile", "maple_v3")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	q, _ = url.ParseQuery((*got)[len(*got)-1].query)
	if q.Get("left") != "a,b" || q.Get("right") != "c" || q.Get("designLeft") != "x" || q.Get("designRight") != "y" || q.Get("simulateEq") != "true" ||
		q.Get("tol") != "30-200:3,200-10000:2" || q.Get("speakerLeft") != "s" || q.Get("eq") != "room" || q.Get("profile") != "maple_v3" {
		t.Fatalf("query %v", q)
	}
	code, out, _ = runCLI(t, gw.URL, "--json", "validate", "--group", "after")
	var v map[string]any
	if code != 0 || json.Unmarshal([]byte(out), &v) != nil || v["pass"] != false {
		t.Fatalf("json: %d %q", code, out)
	}
	for _, args := range [][]string{
		{"validate"},
		{"validate", "--group", "g", "--left", "a"},
		{"validate", "--left", "a", "--design-group", "g", "--design-left", "x"},
		{"validate", "--left", "a", "--tol", "nonsense"},
	} {
		if code, _, _ := runCLI(t, gw.URL, args...); code != 2 {
			t.Errorf("%v: exit %d, want a usage error", args, code)
		}
	}
}

// A live session's measurement of both speakers together lists as L+R, its session's command checks it with
// --both, and the report prints it as both speakers.
func TestTheCLIShowsBothSpeakersTogether(t *testing.T) {
	ms := `{"measurements":[{"id":"20261114-184809-chLR","name":"t x Both","channel":-3,"at":"2026-11-14T18:48:09Z","origin":"live","context":{"purpose":"validation","tag":"live:s1"}}],
"sessions":[{"id":"s-1","from":"2026-11-14T18:48:09Z","to":"2026-11-14T18:48:09Z","known":true,"purposes":["validation"],"count":3,"ids":[],"left":["a"],"right":["b"],"both":["20261114-184809-chLR"],"validated":true,"validationLeft":["a"],"validationRight":["b"],"validationBoth":["20261114-184809-chLR"]}],"gapMin":30}`
	rep := `{"validation":{"left":[],"right":[],"both":["c"]},"profile":{},"eq":{"source":"context","bands":[]},
"sides":[{"channel":"LR","levelDb":-30,"members":[{"id":"c"}],"bands":[{"hz":40,"toleranceDb":3,"measuredDb":1,"targetDb":0,"deviationDb":1,"pass":true}],"decay":{}}],
"summary":["Pass: every check is within its limits."],"pass":true,"notes":[]}`
	gw, got := fakeGateway(t, map[string]string{"GET /api/measurements": ms, "GET /api/validate": rep})
	code, out, errs := runCLI(t, gw.URL, "measure", "ls")
	if code != 0 || !strings.Contains(out, "L+R (both together)") {
		t.Fatalf("ls: %d %s\n%s", code, errs, out)
	}
	_, out, _ = runCLI(t, gw.URL, "measure", "ls", "--sessions")
	if !strings.Contains(out, "odx validate --left a --right b --both 20261114-184809-chLR") {
		t.Fatalf("sessions:\n%s", out)
	}
	code, out, errs = runCLI(t, gw.URL, "validate", "--both", "c")
	if q, _ := url.ParseQuery((*got)[len(*got)-1].query); code != 0 || q.Get("both") != "c" {
		t.Fatalf("validate --both: %d %s %v", code, errs, q)
	}
	if !strings.Contains(out, "Both speakers (L+R), 1 positions") {
		t.Fatalf("report:\n%s", out)
	}
}

func TestSweepAndRecordingCarryTheirContext(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/measure/sweep": `{"id":"m1","name":"x","channel":-1,"levelDb":-32}`})
	code, _, errs := runCLI(t, gw.URL, "measure", "sweep", "L", "--level", "-32", "--on", "2", "--profile-filter", "--tag", "cmp-1", "--purpose", "validation")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	if body["filter"] != "profile" || body["tag"] != "cmp-1" || body["purpose"] != "validation" || len(body["filterChannels"].([]any)) != 1 {
		t.Fatalf("body %v", body)
	}
	if code, _, _ := runCLI(t, gw.URL, "measure", "sweep", "L", "--level", "-32", "--profile-filter"); code != 2 {
		t.Errorf("--profile-filter without --on: exit %d", code)
	}
	if code, _, _ := runCLI(t, gw.URL, "measure", "sweep", "2", "--level", "-32", "--purpose", "maybe"); code != 2 {
		t.Errorf("bad purpose: exit %d", code)
	}
}
