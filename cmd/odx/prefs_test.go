package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// labelledState is stateJSON with the input names a gateway reports: optical1 named "minidisc" on the unit, coax named
// "TV" locally.
var labelledState = strings.Replace(stateJSON, `"source":"optical1",`, `"source":"optical1","sourceLabels":{
"streaming":{"label":"Streaming","origin":"default"},"rca":{"label":"RCA","origin":"default"},"optical2":{"label":"Optical 2","origin":"default"},
"xlr":{"label":"XLR","origin":"default"},"usb":{"label":"USB","origin":"default"},"coax":{"label":"TV","origin":"local"},
"phono":{"label":"Phono","origin":"default"},"optical1":{"label":"minidisc","origin":"unit","unit":"minidisc"},"aes":{"label":"AES","origin":"default"}},`, 1)

const prefsJSON = `{"version":1,"favourites":{"profile":["listening room"],"eqset":["micstand"]},
"notes":{"profile":{"listening room":[{"id":"n1","text":"warmer than the micstand","at":"2026-11-10T19:01:00Z","author":"Alex's phone"}]},
"eqset":{},"compare":{"c1":[{"id":"n2","text":"B wider","at":"2026-11-10T19:30:00Z","edited":"2026-11-10T19:31:00Z"}]},"measurement":{}},
"orphans":[{"id":"o1","kind":"profile","name":"old","favourite":true,"notes":[{"id":"n3","text":"gone","at":"2026-11-09T10:00:00Z"}],"removed":"2026-11-10T10:00:00Z","reason":"no longer on the unit"}],
"sourceLabels":{"coax":"TV"}}`

func sentLines(got *[]recorded) []string {
	var out []string
	for _, r := range *got {
		if r.method != "GET" {
			out = append(out, r.method+" "+r.path+" "+r.body)
		}
	}
	return out
}

func TestFavouriteAndNoteCommandsSendTheirRequests(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"GET /api/prefs": prefsJSON, "POST /api/prefs/notes": `{"id":"n9","kind":"profile","name":"listening room","text":"x","at":"2026-11-10T20:00:00Z"}`})
	t.Setenv("ODX_AUTHOR", "")
	for _, s := range [][]string{
		{"fav", "add", "profile", "listening", "room"},
		{"fav", "rm", "eq", "micstand"},
		{"note", "add", "profile", "listening room", "warmer", "than", "the", "micstand"},
		{"note", "add", "eq", "micstand", "boomy", "--author", "Mac"},
		{"note", "add", "compare", "c1", "B wider"},
		{"note", "add", "measurement", "20261110-190000-chL", "mic low"},
		{"note", "edit", "n1", "warmer still"},
		{"note", "rm", "n1"},
		{"note", "orphans", "clear", "o1"},
		{"note", "orphans", "clear"},
		{"note", "orphans", "restore", "o1"},
		{"note", "orphans", "restore", "o1", "listening room"},
		{"source", "rename", "opt1", "MiniDisc", "Pro"},
		{"source", "rename", "minidisc", "--reset"},
		{"peq", "rename", "micstand", "micstand 9 Nov"},
	} {
		if code, _, errs := runCLI(t, gw.URL, s...); code != 0 {
			t.Fatalf("%v: exit %d %s", s, code, errs)
		}
	}
	want := []string{
		`PUT /api/prefs/favourite {"kind":"profile","name":"listening room","on":true}`,
		`PUT /api/prefs/favourite {"kind":"eqset","name":"micstand","on":false}`,
		`POST /api/prefs/notes {"kind":"profile","name":"listening room","text":"warmer than the micstand"}`,
		`POST /api/prefs/notes {"author":"Mac","kind":"eqset","name":"micstand","text":"boomy"}`,
		`POST /api/prefs/notes {"kind":"compare","name":"c1","text":"B wider"}`,
		`POST /api/prefs/notes {"kind":"measurement","name":"20261110-190000-chL","text":"mic low"}`,
		`PUT /api/prefs/notes/n1 {"text":"warmer still"}`,
		`DELETE /api/prefs/notes/n1 {}`,
		`DELETE /api/prefs/orphans/o1 {}`,
		`DELETE /api/prefs/orphans {}`,
		`POST /api/prefs/orphans/o1/restore {}`,
		`POST /api/prefs/orphans/o1/restore {"name":"listening room"}`,
		`PUT /api/prefs/source-label {"label":"MiniDisc Pro","source":"opt1"}`,
		`PUT /api/prefs/source-label {"label":null,"source":"minidisc"}`,
		`POST /api/peq/sets/micstand/rename {"to":"micstand 9 Nov"}`,
	}
	if sent := sentLines(got); strings.Join(sent, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sent:\n%s\nwant:\n%s", strings.Join(sent, "\n"), strings.Join(want, "\n"))
	}
}

func TestNoteAuthorDefaultsToTheEnvironment(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/prefs/notes": `{"id":"n9","text":"x","at":"2026-11-10T20:00:00Z"}`})
	t.Setenv("ODX_AUTHOR", "studio mac")
	if code, _, errs := runCLI(t, gw.URL, "note", "add", "profile", "listening room", "x"); code != 0 {
		t.Fatal(errs)
	}
	if s := sentLines(got); len(s) != 1 || !strings.Contains(s[0], `"author":"studio mac"`) {
		t.Fatalf("%v", s)
	}
}

func TestFavouriteAndNoteListings(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/prefs": prefsJSON})
	_, out, errs := runCLI(t, gw.URL, "fav")
	for _, want := range []string{"profile  listening room", "eq       micstand"} {
		if !strings.Contains(out, want) {
			t.Errorf("fav lacks %q:\n%s%s", want, out, errs)
		}
	}
	_, out, _ = runCLI(t, gw.URL, "note", "ls")
	for _, want := range []string{"profile listening room", "warmer than the micstand", "Alex's phone", "n1", "compare c1", "B wider", "(edited)"} {
		if !strings.Contains(out, want) {
			t.Errorf("note ls lacks %q:\n%s", want, out)
		}
	}
	_, out, _ = runCLI(t, gw.URL, "note", "ls", "compare", "c1")
	if strings.Contains(out, "warmer") || !strings.Contains(out, "B wider") {
		t.Errorf("note ls compare c1:\n%s", out)
	}
	_, out, _ = runCLI(t, gw.URL, "note", "orphans")
	for _, want := range []string{"o1", "profile old", "no longer on the unit", "gone", "favourite"} {
		if !strings.Contains(out, want) {
			t.Errorf("orphans lacks %q:\n%s", want, out)
		}
	}
}

func TestSourceShowsNames(t *testing.T) {
	gw, _ := fakeGateway(t, map[string]string{"GET /api/state": labelledState})
	_, out, _ := runCLI(t, gw.URL, "source")
	for _, want := range []string{"* optical1", "minidisc (unit)", "  coax", "TV (local)", "  optical2", "Optical 2\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("source lacks %q:\n%s", want, out)
		}
	}
	_, out, _ = runCLI(t, gw.URL, "status")
	if !strings.Contains(out, "source   minidisc (optical1)") {
		t.Errorf("status:\n%s", out)
	}
}

func TestSelectingASourceByNameSaysWhichInput(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/source": `{"source":"optical1","label":"minidisc"}`})
	code, out, errs := runCLI(t, gw.URL, "source", "Minidisc")
	if code != 0 || !strings.Contains(out, "source: minidisc (optical1)") {
		t.Fatalf("exit %d %q %s", code, out, errs)
	}
	if s := sentLines(got); len(s) != 1 || s[0] != `POST /api/source {"source":"Minidisc"}` {
		t.Fatalf("%v", s)
	}
}

func TestPrefsCommandsRefuseBadUsage(t *testing.T) {
	gw, got := fakeGateway(t, nil)
	for _, s := range [][]string{
		{"fav", "add", "measurement", "m1"}, {"fav", "add", "profile"}, {"fav", "toggle", "profile", "x"},
		{"note", "add", "profile", "x"}, {"note", "add", "speaker", "x", "text"}, {"note", "edit", "n1"}, {"note", "rm"},
		{"source", "rename", "opt1"}, {"peq", "rename", "only-one"},
	} {
		if code, _, _ := runCLI(t, gw.URL, s...); code != 2 {
			t.Errorf("%v: exit %d, want 2", s, code)
		}
	}
	if s := sentLines(got); len(s) != 0 {
		t.Fatalf("bad usage reached the gateway: %v", s)
	}
}

func TestPrefsFileSitsBesideTheMeasurementsDirAndNeverInIt(t *testing.T) {
	if got, want := defaultPrefsPath(), filepath.Join(filepath.Dir(defaultDataDir()), "prefs.json"); got != want {
		t.Fatalf("defaultPrefsPath = %q, want %q", got, want)
	}
	data := filepath.Join(t.TempDir(), "measurements")
	var errb bytes.Buffer
	if code := serve([]string{"--data-dir", data, "--prefs", filepath.Join(data, "prefs.json"), "--listen", "127.0.0.1:0", "--mcp", "off"}, &errb); code != 2 || !strings.Contains(errb.String(), "--prefs") {
		t.Fatalf("exit %d, %q", code, errb.String())
	}
}
