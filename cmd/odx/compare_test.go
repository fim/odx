package main

import (
	"strings"
	"testing"
)

const labelledView = `{"id":"c1","mode":"ab","blind":false,"active":true,"created":"2026-11-10T20:00:00Z","seat":{"left":"L1","right":"R1"},
"labels":[{"label":"A","contender":{"profile":"maple_a1_room","eq":"micstand 9 Nov"},"name":"maple_a1_room@micstand 9 Nov","loudnessDb":-20.4,"predictedDb":-0.6,"trimDb":0,"offsetDb":-0.6},
{"label":"B","contender":{"profile":"maple_v3_micstand","eq":"micstand 9 Nov"},"name":"maple_v3_micstand@micstand 9 Nov","loudnessDb":-21,"predictedDb":0,"trimDb":0,"offsetDb":0}]}`

const abxDone = `{"id":"c1","mode":"abx","blind":true,"active":false,"created":"2026-11-10T20:00:00Z","ended":"2026-11-10T20:10:00Z","seat":{"left":"L1","right":"R1"},
"labels":[{"label":"A","name":"maple_a1_room@micstand 9 Nov","trimDb":0,"offsetDb":-0.6},{"label":"B","name":"maple_v3_micstand@micstand 9 Nov","trimDb":0,"offsetDb":0},{"label":"X","trimDb":0}],
"abx":{"trials":2,"answered":2,"correct":2,"pValue":0.25,"log":[{"n":1,"x":"A","answer":"A","correct":true},{"n":2,"x":"B","answer":"B","correct":true}]}}`

func TestCompareNewSendsTheContendersAndShowsTheOffsets(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{"POST /api/compare": labelledView})
	code, out, errs := runCLI(t, gw.URL, "compare", "new", "--a", "maple_a1_room@micstand 9 Nov", "--b", "maple_v3_micstand@micstand 9 Nov", "--seat", "L1,R1")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	want := `{"contenders":[{"profile":"maple_a1_room","eq":"micstand 9 Nov"},{"profile":"maple_v3_micstand","eq":"micstand 9 Nov"}],"mode":"ab","seat":{"left":"L1","right":"R1"}}`
	if len(*got) != 1 || (*got)[0].path != "/api/compare" || (*got)[0].body != want {
		t.Fatalf("sent %+v\nwant %s", *got, want)
	}
	for _, s := range []string{"c1", "A  maple_a1_room@micstand 9 Nov", "-0.6 dB", "odx compare play c1 A"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}

func TestCompareNewModes(t *testing.T) {
	for args, want := range map[string]string{
		"--blind":                       `"mode":"blind"`,
		"--abx --trials 12":             `"mode":"abx","trials":12`,
		"--c listening room:bypass@off": `{"profile":"listening room","bypass":true,"eq":"off"}`,
	} {
		gw, got := fakeGateway(t, map[string]string{"POST /api/compare": labelledView})
		argv := append([]string{"compare", "new", "--a", "x", "--b", "y"}, splitArgs(args)...)
		if code, _, errs := runCLI(t, gw.URL, argv...); code != 0 {
			t.Fatalf("%s: exit %d %s", args, code, errs)
		}
		if !strings.Contains((*got)[0].body, want) {
			t.Errorf("%s sent %s, want %s in it", args, (*got)[0].body, want)
		}
	}
	gw, got := fakeGateway(t, nil)
	for _, argv := range [][]string{
		{"compare", "new", "--a", "x"},
		{"compare", "new", "--a", "x:loud", "--b", "y"},
		{"compare", "new", "--a", "x", "--b", "y", "--blind", "--abx"},
		{"compare", "new", "--a", "x", "--b", "y", "--seat", "L1"},
		{"compare", "play", "c1"},
	} {
		if code, _, _ := runCLI(t, gw.URL, argv...); code != 2 {
			t.Errorf("%v: exit %d, want usage", argv, code)
		}
	}
	if len(*got) != 0 {
		t.Fatalf("bad commands reached the gateway: %+v", *got)
	}
}

// splitArgs splits on spaces, keeping "listening room:bypass@off" whole after --c.
func splitArgs(s string) []string {
	if v, ok := strings.CutPrefix(s, "--c "); ok {
		return []string{"--c", v}
	}
	return strings.Fields(s)
}

func TestComparePlayTrimEnd(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"POST /api/compare/c1/select": `{"comparison":` + labelledView + `,"baseDb":-30,"masterDb":-30.5,"offsetDb":-0.6}`,
		"POST /api/compare/c1/trim":   labelledView,
		"POST /api/compare/c1/end":    abxDone,
	})
	code, out, errs := runCLI(t, gw.URL, "compare", "play", "c1", "a")
	if code != 0 || !strings.Contains(out, "base -30.0 dB") || !strings.Contains(out, "Master -30.5 dB") {
		t.Fatalf("play: %d %q %s", code, out, errs)
	}
	if code, _, errs := runCLI(t, gw.URL, "compare", "trim", "c1", "B", "-0.5"); code != 0 {
		t.Fatalf("trim: %d %s", code, errs)
	}
	code, out, _ = runCLI(t, gw.URL, "compare", "end", "c1")
	if code != 0 || !strings.Contains(out, "2 of 2") || !strings.Contains(out, "p = 0.25") {
		t.Fatalf("end: %d %q", code, out)
	}
	want := []string{`/api/compare/c1/select {"label":"a"}`, `/api/compare/c1/trim {"db":-0.5,"label":"B"}`, `/api/compare/c1/end {}`}
	for i, w := range want {
		if (*got)[i].path+" "+(*got)[i].body != w {
			t.Errorf("request %d = %s %s, want %s", i, (*got)[i].path, (*got)[i].body, w)
		}
	}
}

func TestCompareABXIsInteractive(t *testing.T) {
	gw, got := fakeGateway(t, map[string]string{
		"GET /api/compare/c1":         labelledView,
		"POST /api/compare/c1/abx":    strings.Replace(labelledView, `"mode":"ab"`, `"mode":"abx","abx":{"trials":2,"answered":0,"trial":1}`, 1),
		"POST /api/compare/c1/select": `{"comparison":{"id":"c1","mode":"abx","labels":[]},"baseDb":-30}`,
		"POST /api/compare/c1/answer": abxDone,
	})
	stdin = strings.NewReader("x\na\nwhat\n=a\n")
	defer func() { stdin = nil }()
	code, out, errs := runCLI(t, gw.URL, "compare", "abx", "c1", "--trials", "2")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	var paths []string
	for _, r := range *got {
		paths = append(paths, r.method+" "+r.path+" "+r.body)
	}
	want := []string{
		"GET /api/compare/c1 ", `POST /api/compare/c1/abx {"trials":2}`,
		`POST /api/compare/c1/select {"label":"X"}`, `POST /api/compare/c1/select {"label":"A"}`,
		`POST /api/compare/c1/answer {"answer":"A"}`,
	}
	if strings.Join(paths, "\n") != strings.Join(want, "\n") {
		t.Fatalf("requests:\n%s\nwant:\n%s", strings.Join(paths, "\n"), strings.Join(want, "\n"))
	}
	for _, s := range []string{"Trial 1 of 2", "2 of 2", "p = 0.25", "X was A"} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
}
