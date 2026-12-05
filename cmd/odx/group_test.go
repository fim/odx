package main

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

func TestMeasureGroupCLI(t *testing.T) {
	avg := `{"name":"seat","method":"power","normalize":"band","sides":[{"channel":"L","members":[{"id":"a","name":"seat pos 1 L","offsetDb":0.4},{"id":"b","name":"seat pos 2 L","offsetDb":-0.4}],
"hz":[20,25.2,31.7,40,50.4],"db":[1,2,9.5,3,0],"min":[0,1,8,2,-1],"max":[2,3,11,4,1],"std":[0.5,0.5,1.2,0.6,0.4]}]}`
	gw, got := fakeGateway(t, map[string]string{
		"PUT /api/measure-groups/seat":         `{"name":"seat","left":["a","b"],"right":["c"],"missing":[]}`,
		"GET /api/measure-groups":              `{"groups":[{"name":"seat","left":["a","b"],"right":["c"],"missing":["c"]}]}`,
		"GET /api/measure-groups/seat/average": avg,
	})
	code, out, errs := runCLI(t, gw.URL, "measure", "group", "create", "seat", "--left", "a,b", "--right", "c")
	if code != 0 || !strings.Contains(out, "seat") {
		t.Fatalf("create: %d %q %q", code, out, errs)
	}
	last := (*got)[len(*got)-1]
	var body map[string][]string
	_ = json.Unmarshal([]byte(last.body), &body)
	if last.method != "PUT" || last.path != "/api/measure-groups/seat" || len(body["left"]) != 2 || body["left"][1] != "b" || body["right"][0] != "c" {
		t.Fatalf("create request %+v", last)
	}

	code, out, errs = runCLI(t, gw.URL, "measure", "group")
	if code != 0 || !strings.Contains(out, "seat") || !strings.Contains(out, "missing") {
		t.Fatalf("list: %d %q %q", code, out, errs)
	}

	code, out, errs = runCLI(t, gw.URL, "measure", "group", "show", "seat", "--method", "db", "--normalize", "none", "--centre-weight", "2")
	if code != 0 || !strings.Contains(out, "seat pos 1 L") || !strings.Contains(out, "31.7") && !strings.Contains(out, "32 Hz") {
		t.Fatalf("show: %d %q %q", code, out, errs)
	}
	if !strings.Contains(out, "9.5") || !strings.Contains(out, "1.2") {
		t.Fatalf("show lacks the average or the spread: %q", out)
	}
	if q := (*got)[len(*got)-1].query; !strings.Contains(q, "method=db") || !strings.Contains(q, "normalize=none") || !strings.Contains(q, "centreWeight=2") {
		t.Fatalf("show query %q", q)
	}

	if code, _, _ := runCLI(t, gw.URL, "measure", "group", "rm", "seat"); code != 0 {
		t.Fatalf("rm: %d", code)
	}
	if last := (*got)[len(*got)-1]; last.method != "DELETE" || last.path != "/api/measure-groups/seat" {
		t.Fatalf("rm request %+v", last)
	}

	for _, args := range [][]string{
		{"measure", "group", "create", "seat"},        // no members
		{"measure", "group", "create", "--left", "a"}, // no name
		{"measure", "group", "show"},                  // no name
		{"measure", "group", "frobnicate"},            // unknown
		{"measure", "group", "show", "seat", "--method", "vector"},
	} {
		if code, _, _ := runCLI(t, gw.URL, args...); code != 2 {
			t.Errorf("%v: exit %d, want a usage error", args, code)
		}
	}
}

func TestRoomEQFromAGroupCLI(t *testing.T) {
	preview := `{"sides":[{"channel":"L","group":"seat","members":["a","b"],"levelDb":-28.4,"bands":[{"Fc":38,"dB":-5.5,"Q":4.3,"channel":"L"}],
"before":[{"hz":38,"db":10.1,"target":4,"spreadDb":1}],"after":[{"hz":38,"db":4.6,"target":4,"spreadDb":1}],"skipped":[{"hz":141,"excessDb":2.1,"spreadDb":3.7}]}]}`
	gw, got := fakeGateway(t, map[string]string{"POST /api/roomeq/preview": preview})
	code, out, errs := runCLI(t, gw.URL, "roomeq", "--group", "seat", "--method", "db", "--centre-weight", "2")
	if code != 0 || !strings.Contains(out, "seat") || !strings.Contains(out, "2 positions") || !strings.Contains(out, "141 Hz") {
		t.Fatalf("group preview: %d %q %q", code, out, errs)
	}
	var body map[string]any
	_ = json.Unmarshal([]byte((*got)[len(*got)-1].body), &body)
	avg, _ := body["average"].(map[string]any)
	if body["group"] != "seat" || body["left"] != nil || avg["method"] != "db" || avg["centreWeight"] != 2.0 {
		t.Fatalf("group body %v", body)
	}
	if code, _, _ := runCLI(t, gw.URL, "roomeq", "--group", "seat", "--left", "x"); code != 2 {
		t.Fatalf("group and left together: %d", code)
	}
	if code, _, _ := runCLI(t, gw.URL, "roomeq", "--left", "x", "--method", "db"); code != 2 {
		t.Fatalf("averaging settings without a group: %d", code)
	}
}

func TestGroupsFileSitsBesideTheMeasurementsDir(t *testing.T) {
	if got, want := defaultGroupsPath(), filepath.Join(filepath.Dir(defaultDataDir()), "measurement-groups.json"); got != want {
		t.Fatalf("defaultGroupsPath = %q, want %q", got, want)
	}
}

// offline keeps a serve that gets past its checks (a test failing) away from the real unit, the streamer and any
// local forwarder: every upstream is a closed local port.
var offline = []string{"--unit", "invalid.invalid", "--streamer", "", "--rpc-url", "ws://127.0.0.1:1", "--status-url", "ws://127.0.0.1:1",
	"--levels-url", "ws://127.0.0.1:1", "--diag-url", "http://127.0.0.1:1", "--measure-url", "wss://127.0.0.1:1", "--volumio-url", "http://127.0.0.1:1",
	"--listen", "127.0.0.1:0", "--roon", "off"}

// A relative --data-dir and an absolute file path inside it (or the other way round) are the same place.
func TestInsideDirWhateverTheSpelling(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	abs, err := filepath.Abs("data")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		dir, path string
		inside    bool
	}{
		{"data", filepath.Join(abs, "g.json"), true},
		{abs, "data/g.json", true},
		{"./data/", filepath.Join(abs, "sub", "..", "e.json"), true},
		{abs, "data/../data/e.json", true},
		{abs, abs, true},
		{"data", "data-groups.json", false},
		{"data", filepath.Join(abs, "..", "g.json"), false},
		{abs, "..data/g.json", false},
	} {
		if got := insideDir(c.dir, c.path); got != c.inside {
			t.Errorf("insideDir(%q, %q) = %v, want %v", c.dir, c.path, got, c.inside)
		}
	}
	var errb strings.Builder
	if code := serve(append([]string{"--data-dir", "data", "--groups", filepath.Join(abs, "g.json")}, offline...), &errb); code != 2 {
		t.Fatalf("serve: exit %d: %s", code, errb.String())
	}
}

func TestServeRefusesAGroupsFileInsideTheDataDir(t *testing.T) {
	dir := t.TempDir()
	var errb strings.Builder
	if code := serve(append([]string{"--data-dir", dir, "--groups", filepath.Join(dir, "g.json")}, offline...), &errb); code != 2 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
}
